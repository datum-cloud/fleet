import { chooseValue, selectOptions } from '../test/field-select';
import { beforeEach, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { createMemoryRouter, Outlet, RouterProvider } from 'react-router';
import { CreateCapacityDialog, type InitialDevice } from '../components/create-capacity-dialog';
import type { Device, MachineCapacity, PhysicalRecord } from '../../../shared/fleet-api';

const BMC = { endpoint: 'https://192.0.2.10:443' };
const device: Device = { metadata: { name: 'server-a', namespace: 'default', uid: 'device-1', resourceVersion: '1' }, spec: { claimRef: { name: 'plan' }, bmc: BMC, identity: { model: 'test', serial: 'serial', systemUUID: '11111111-1111-1111-1111-111111111111' } } };
const registeredCapacity = (name: string, uid: string, pool = 'general-metal'): MachineCapacity => ({ metadata: { name: `slot-${uid}`, namespace: 'default', labels: { 'fleet.datumapis.com/capacity-pool': pool } }, spec: { deviceClaimRef: { name: `slot-${uid}` }, deviceRef: { name }, allocationPolicy: 'Disabled', cleaningPolicyRef: { name: '' }, reclaimPolicy: 'Retain' } });
const fetcher = vi.fn<typeof fetch>();

interface ProviderLocation { metadata: { name: string; annotations?: Record<string, string> }; status?: { conditions: { type: string; status: string }[] } }
const place = (name: string, display?: string): ProviderLocation => ({ metadata: { name, ...(display && { annotations: { 'kubernetes.io/display-name': display } }) }, status: { conditions: [{ type: 'Ready', status: 'True' }] } });

interface World { devices?: Device[]; capacities?: MachineCapacity[]; sites?: PhysicalRecord[]; current?: Device; capacitiesDenied?: boolean; locations?: ProviderLocation[] }

function serve({ devices = [device], capacities = [registeredCapacity('server-z', 'device-z')], sites = [], current, capacitiesDenied, locations = [place('us-central-1')] }: World = {}) {
  fetcher.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url.includes('selfsubjectaccessreviews')) return Response.json({ data: { status: { allowed: true } } });
    if (init?.method === 'POST') { const body = JSON.parse(String(init.body)); return Response.json({ data: { ...body, metadata: { ...body.metadata, uid: 'capacity-1' } } }); }
    if (url.includes('/devices?')) return Response.json({ data: { items: devices } });
    if (url.includes('/machinecapacities?')) return capacitiesDenied ? Response.json({ error: 'forbidden' }, { status: 403 }) : Response.json({ data: { items: capacities } });
    if (url.includes('/sites?')) return Response.json({ data: { items: sites } });
    if (url.includes('/locations?')) return Response.json({ data: { items: locations } });
    if (url.includes('?')) return Response.json({ data: { items: [] } });
    const name = url.split('/').pop();
    return Response.json({ data: current ?? devices.find(item => item.metadata.name === name) ?? device });
  });
}

beforeEach(() => {
  fetcher.mockReset(); vi.stubGlobal('fetch', fetcher);
  serve();
});

function renderDialog(onRegistered = vi.fn(), initialDevice?: InitialDevice) {
  const router = createMemoryRouter([{ id: 'layouts/milo.layout', path: '/', loader: () => ({ user: { metadata: { uid: 'operator-1' } } }), element: <Outlet />, children: [{ index: true, element: <CreateCapacityDialog onRegistered={onRegistered} initialDevice={initialDevice} /> }] }]);
  render(<RouterProvider router={router} />);
  return router;
}

async function openDialog(onRegistered = vi.fn(), initialDevice?: InitialDevice) {
  renderDialog(onRegistered, initialDevice);
  const trigger = await screen.findByRole('button', { name: 'Register server' });
  await waitFor(() => expect(trigger).toBeEnabled()); fireEvent.click(trigger);
  return within(await screen.findByTestId('fleet-plugin-register-devices'));
}

/** Each listed server as the reader sees it: its accessible name and whether it can be chosen. */
function listed(list: ReturnType<typeof within>): [string | null, boolean][] {
  return list.queryAllByRole('radio').map((radio: HTMLElement): [string | null, boolean] => [radio.getAttribute('aria-label'), !radio.hasAttribute('disabled')]);
}

async function openForm(onRegistered = vi.fn()) {
  const list = await openDialog(onRegistered);
  fireEvent.click(list.getByRole('radio', { name: 'server-a' }));
  // The only existing pool is chosen for the reader.
  await waitFor(() => expect(screen.getByLabelText('Pool')).toHaveTextContent('general-metal'));
  return list;
}

it('registers the chosen server into the chosen pool through a real host session fence, saying what that does', async () => {
  const onRegistered = vi.fn();
  await openForm(onRegistered);
  expect(screen.getByRole('dialog')).not.toHaveTextContent('Disabled/Retain');
  expect(screen.getByTestId('fleet-plugin-register-effect')).toHaveTextContent('Adds server-a to general-metal, not for sale until it is put up for sale. Nothing on the server changes.');
  fireEvent.click(screen.getByRole('button', { name: 'Register' }));
  await waitFor(() => expect(onRegistered).toHaveBeenCalledTimes(1));
  const writes = fetcher.mock.calls.filter(([url, init]) => String(url).includes('machinecapacities?') && init?.method === 'POST');
  expect(writes).toHaveLength(1);
  expect(JSON.parse(String(writes[0][1]!.body)).metadata.labels).toEqual({ 'fleet.datumapis.com/capacity-pool': 'general-metal' });
  expect(screen.queryByRole('checkbox')).toBeNull();
});

it('registers into a new pool typed by name', async () => {
  const onRegistered = vi.fn();
  await openForm(onRegistered);
  chooseValue(screen.getByLabelText('Pool'), 'new pool');
  const name = screen.getByLabelText('New pool name');
  fireEvent.change(name, { target: { value: 'bad pool!' } });
  expect(screen.getByRole('button', { name: 'Register' })).toBeDisabled();
  fireEvent.change(name, { target: { value: 'edge-metal' } });
  expect(screen.getByTestId('fleet-plugin-register-effect')).toHaveTextContent('Adds server-a to edge-metal');
  fireEvent.click(screen.getByRole('button', { name: 'Register' }));
  await waitFor(() => expect(onRegistered).toHaveBeenCalledTimes(1));
  const [, init] = fetcher.mock.calls.find(([url, init]) => String(url).includes('machinecapacities') && init?.method === 'POST')!;
  expect(JSON.parse(String(init!.body)).metadata.labels).toEqual({ 'fleet.datumapis.com/capacity-pool': 'edge-metal' });
});

it('lists only servers no capacity names, registrable first, each blocked one with what to do', async () => {
  const server = (name: string, uid: string, identity: Partial<Device['spec']['identity']> = {}, extra: Partial<Device['spec']> = {}): Device => ({
    metadata: { name, namespace: 'default', uid, resourceVersion: '1' },
    spec: { claimRef: { name: 'plan' }, bmc: BMC, identity: { model: 'Example 1U', serial: `serial-${uid}`, systemUUID: `${uid.slice(-1).repeat(8)}-1111-1111-1111-111111111111`, ...identity }, ...extra },
  });
  const pdu: Device = { metadata: { name: 'pdu-a01', namespace: 'default', uid: 'pdu-1', resourceVersion: '1' }, spec: { claimRef: { name: 'plan' }, identity: { model: 'Example PDU', serial: 'pdu-serial', systemUUID: '99999999-1111-1111-1111-111111111111' } } };
  serve({
    devices: [
      server('srv-10', 'device-a'),
      server('srv-02', 'device-b', { serial: undefined }),
      server('srv-01', 'device-c', { systemUUID: undefined }),
      server('srv-03', 'device-d'),
      server('srv-04', 'device-e', {}, { lifecycle: 'Decommissioning' }),
      server('srv-already', 'device-f'),
      pdu,
    ],
    capacities: [registeredCapacity('srv-already', 'device-f')],
  });
  const list = await openDialog();
  expect(listed(list)).toEqual([
    ['srv-03', true],
    ['srv-10', true],
    ['srv-01: Record its system UUID', false],
    ['srv-02: Record its serial number', false],
    ['srv-04: Set the Device Active (it is Decommissioning)', false],
  ]);
  expect(list.queryByText('pdu-a01')).toBeNull();
  expect(list.queryByText('srv-already')).toBeNull();
});

it('searches servers by name, site and model', async () => {
  const site: PhysicalRecord = { kind: 'Site', metadata: { name: 'example-site', namespace: 'default', uid: 'site-1' }, spec: { displayName: 'Example site', code: 'EX1', facilityRefs: [{ name: 'example-facility' }] } };
  const placed: Device = { ...device, metadata: { ...device.metadata, name: 'server-b', uid: 'device-2' }, spec: { ...device.spec, identity: { ...device.spec.identity, model: 'Other 2U', serial: 'serial-b', systemUUID: '22222222-2222-2222-2222-222222222222' }, reportedPlacement: { revision: 1, observedAt: '2026-01-01T00:00:00Z', reason: 'test', reference: 'test', facilityRef: { name: 'example-facility' } } } };
  serve({ devices: [device, placed], sites: [site] });
  const list = await openDialog();
  await waitFor(() => expect(list.getByText('EX1 · Other 2U')).toBeInTheDocument());
  const search = screen.getByRole('searchbox', { name: 'Search servers by name, site or model' });
  for (const [term, names] of [['ex1', ['server-b']], ['other 2u', ['server-b']], ['server-a', ['server-a']], ['nothing', []]] as const) {
    fireEvent.change(search, { target: { value: term } });
    expect(listed(list).map(([name]) => name)).toEqual(names);
  }
  expect(list.getByText('No server matches.')).toBeInTheDocument();
});

it('preselects the Device a Device page passes, or searches for it when it cannot be registered yet', async () => {
  await openDialog(vi.fn(), { namespace: 'default', name: 'server-a' });
  await waitFor(() => expect(screen.getByRole('radio', { name: 'server-a' })).toHaveAttribute('data-state', 'checked'));
});

it('shows a blocked preselected Device with what is missing', async () => {
  const partial: Device = { ...device, spec: { ...device.spec, identity: { model: 'test', serial: 'serial' } } };
  serve({ devices: [partial, { ...device, metadata: { ...device.metadata, name: 'server-c', uid: 'device-3' }, spec: { ...device.spec, identity: { ...device.spec.identity, serial: 'serial-c', systemUUID: '33333333-3333-3333-3333-333333333333' } } }] });
  const list = await openDialog(vi.fn(), { namespace: 'default', name: 'server-a' });
  await waitFor(() => expect(screen.getByRole('searchbox', { name: /Search servers/ })).toHaveValue('server-a'));
  expect(listed(list)).toEqual([['server-a: Record its system UUID', false]]);
});

async function openEmpty(world: World) {
  serve(world);
  renderDialog();
  const trigger = await screen.findByRole('button', { name: 'Register server' });
  await waitFor(() => expect(trigger).toBeEnabled()); fireEvent.click(trigger);
  return screen.findByTestId('fleet-plugin-register-empty');
}

it('blocks registration when registered capacity cannot be read, in one line with Read again', async () => {
  const line = await openEmpty({ capacitiesDenied: true });
  expect(line).toHaveTextContent(/^Registered servers could not be read: Permission denied \(403\)\. Read again$/);
  expect(line).toHaveAttribute('role', 'alert');
  expect(screen.queryByTestId('fleet-plugin-register-devices')).toBeNull();
  expect(screen.queryByLabelText('Pool')).toBeNull();
  expect(screen.getByRole('button', { name: 'Register' })).toBeDisabled();
  // Read again reads once more, and the list follows when the read answers.
  serve();
  fireEvent.click(within(line).getByRole('button', { name: 'Read again' }));
  expect(await screen.findByTestId('fleet-plugin-register-devices')).toBeInTheDocument();
  expect(screen.queryByTestId('fleet-plugin-register-empty')).toBeNull();
});

it('says in one line, with Read again, when inventory cannot be read', async () => {
  serve();
  const original = fetcher.getMockImplementation()!;
  fetcher.mockImplementation(async (input, init) => (String(input).includes('/devices?') ? Response.json({ error: 'boom' }, { status: 500 }) : original(input, init)));
  renderDialog();
  const trigger = await screen.findByRole('button', { name: 'Register server' });
  await waitFor(() => expect(trigger).toBeEnabled()); fireEvent.click(trigger);
  const line = await screen.findByTestId('fleet-plugin-register-empty');
  expect(line).toHaveTextContent(/^Inventory could not be read: Read failed \(500\)\. Read again$/);
  expect(screen.getByRole('button', { name: 'Register' })).toBeDisabled();
});

it('says where servers come from when inventory has none, in one line, with nothing to search or pick', async () => {
  const line = await openEmpty({ devices: [{ ...device, spec: { ...device.spec, bmc: undefined } }] });
  expect(line).toHaveTextContent(/^No servers yet\. Add one with its BMC address in Inventory\.$/);
  expect(screen.queryByRole('searchbox')).toBeNull();
  expect(screen.queryByLabelText('Pool')).toBeNull();
  expect(screen.getByRole('button', { name: 'Register' })).toBeDisabled();
});

it('does not offer registration without a verified host session', async () => {
  serve({ devices: [] });
  // No host layout route, so no staff session: the trigger is disabled, says why, and opens nothing.
  const router = createMemoryRouter([{ path: '/plugins/:slug', element: <CreateCapacityDialog /> }], { initialEntries: ['/plugins/metal-datumapis-com'] });
  render(<RouterProvider router={router} />);
  const trigger = await screen.findByRole('button', { name: 'Register server' });
  expect(trigger).toBeDisabled();
  expect(trigger).toHaveAccessibleDescription('Registration unavailable: a verified staff session is required.');
  fireEvent.click(trigger);
  expect(screen.queryByRole('dialog')).toBeNull();
});

it('links Inventory to adding a server on a plugin page', async () => {
  serve({ devices: [] });
  const router = createMemoryRouter([{ id: 'layouts/milo.layout', path: '/', loader: () => ({ user: { metadata: { uid: 'operator-1' } } }), element: <Outlet />, children: [{ path: 'plugins/:slug', element: <CreateCapacityDialog /> }] }], { initialEntries: ['/plugins/metal-datumapis-com'] });
  render(<RouterProvider router={router} />);
  const trigger = await screen.findByRole('button', { name: 'Register server' });
  await waitFor(() => expect(trigger).toBeEnabled()); fireEvent.click(trigger);
  const line = await screen.findByTestId('fleet-plugin-register-empty');
  expect(within(line).getByRole('link', { name: 'Inventory' })).toHaveAttribute('href', '/plugins/metal-datumapis-com/inventory/create/device');
});

it('says every server is registered, and where new ones come from, in one line', async () => {
  const line = await openEmpty({ capacities: [registeredCapacity('server-a', 'device-1')] });
  expect(line).toHaveTextContent(/^Every server is registered\. Add new ones in Inventory\.$/);
  expect(screen.queryByTestId('fleet-plugin-register-devices')).toBeNull();
  expect(screen.getByRole('button', { name: 'Register' })).toBeDisabled();
});

it('leaves no message beside the trigger after a confirmed registration', async () => {
  await openForm();
  fireEvent.click(screen.getByRole('button', { name: 'Register' }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  expect(screen.queryByRole('alert')).toBeNull();
  expect(screen.queryByText(/Registered plan/)).toBeNull();
});

it('gives a denied trigger its reason in a popover beside it, not page text or a tooltip', async () => {
  fetcher.mockImplementation(async () => Response.json({ data: { status: { allowed: false } } }));
  renderDialog();
  const trigger = await screen.findByRole('button', { name: 'Register server' });
  await waitFor(() => expect(trigger).toHaveAccessibleDescription('Registration denied or unavailable for this session.'));
  expect(trigger).toBeDisabled();
  expect(trigger.parentElement).not.toHaveAttribute('title');
  const why = screen.getByTestId('fleet-plugin-unavailable-reason');
  fireEvent.click(why);
  expect(await screen.findByTestId('fleet-plugin-unavailable-reason-popover')).toHaveTextContent('Registration denied or unavailable for this session.');
  expect(screen.queryByRole('alert')).toBeNull();
});

it('visible blur/focus is a no-op for the selected baseline and draft', async () => {
  await openForm();
  const before = fetcher.mock.calls.length;
  fireEvent(window, new Event('blur')); fireEvent(window, new Event('focus'));
  expect(screen.getByRole('radio', { name: 'server-a' })).toHaveAttribute('data-state', 'checked');
  expect(screen.getByTestId('fleet-plugin-register-effect')).toHaveAttribute('title', expect.stringContaining('Creates MachineCapacity plan,'));
  expect(fetcher.mock.calls).toHaveLength(before);
});

it('keeps unknown completion in the form and prevents retry and rollback', async () => {
  await openForm();
  fetcher.mockImplementation(async (input, init) => {
    if (String(input).includes('selfsubjectaccessreviews')) return Response.json({ data: { status: { allowed: true } } });
    if (init?.method === 'POST') throw new Error('network lost');
    return Response.json({ data: device });
  });
  fireEvent.click(screen.getByRole('button', { name: 'Register' }));
  expect(await screen.findByText(/Check whether capacity plan exists/)).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Register' })).toBeDisabled();
  expect(screen.getByRole('radio', { name: 'server-a' })).toHaveAttribute('data-state', 'checked');
  expect(fetcher.mock.calls.some(([, init]) => init?.method === 'DELETE')).toBe(false);
});

it('lists a Device without a uid as a disabled choice', async () => {
  const unidentified: Device = { metadata: { name: 'server-b', namespace: 'default' }, spec: { ...device.spec, identity: { model: 'test', serial: 'serial-b', systemUUID: '22222222-2222-2222-2222-222222222222' } } };
  serve({ devices: [device, unidentified] });
  const list = await openDialog();
  expect(listed(list)).toEqual([['server-a', true], ['server-b: Reload inventory: the Device record is incomplete', false]]);
  expect(screen.getByRole('button', { name: 'Register' })).toBeDisabled();
});

it('lists servers by display name, with the record name as the tooltip, and registers by record name', async () => {
  const named: Device = { ...device, metadata: { ...device.metadata, name: 'importer-0123456789abcdef0123' }, spec: { ...device.spec, displayName: 'Example server 01' } };
  serve({ devices: [named] });
  const onRegistered = vi.fn();
  const list = await openDialog(onRegistered);
  const radio = list.getByRole('radio', { name: 'Example server 01' });
  expect(radio.closest('label')).toHaveAttribute('title', 'importer-0123456789abcdef0123');
  fireEvent.click(radio);
  await waitFor(() => expect(screen.getByLabelText('Pool')).toHaveTextContent('general-metal'));
  fireEvent.click(screen.getByRole('button', { name: 'Register' }));
  await waitFor(() => expect(onRegistered).toHaveBeenCalledTimes(1));
  const [, init] = fetcher.mock.calls.find(([url, init]) => String(url).includes('machinecapacities') && init?.method === 'POST')!;
  expect(JSON.parse(String(init!.body)).spec.deviceRef).toEqual({ name: 'importer-0123456789abcdef0123' });
});

it('adds the record name to servers that share a display name, and registers the one chosen', async () => {
  const alike = (name: string, uid: string, serial: string): Device => ({ ...device, metadata: { ...device.metadata, name, uid }, spec: { ...device.spec, displayName: 'Example server 01', identity: { ...device.spec.identity, serial, systemUUID: `${uid.slice(-1).repeat(8)}-1111-1111-1111-111111111111` } } });
  const first = alike('example-server-a', 'device-1', 'serial-a');
  const second = alike('example-server-b', 'device-2', 'serial-b');
  const distinct: Device = { ...device, metadata: { ...device.metadata, name: 'example-server-c', uid: 'device-3' }, spec: { ...device.spec, displayName: 'Example server 03', identity: { ...device.spec.identity, serial: 'serial-c', systemUUID: '33333333-3333-3333-3333-333333333333' } } };
  serve({ devices: [first, second, distinct] });
  const onRegistered = vi.fn();
  const list = await openDialog(onRegistered);
  expect(listed(list)).toEqual([
    ['Example server 01 · example-server-a', true],
    ['Example server 01 · example-server-b', true],
    ['Example server 03', true],
  ]);
  fireEvent.click(list.getByRole('radio', { name: 'Example server 01 · example-server-b' }));
  await waitFor(() => expect(screen.getByLabelText('Pool')).toHaveTextContent('general-metal'));
  expect(selectOptions(screen.getByLabelText('Pool')).map(option => option.text)).toEqual(['general-metal', 'New pool…']);
  fireEvent.click(screen.getByRole('button', { name: 'Register' }));
  await waitFor(() => expect(onRegistered).toHaveBeenCalledTimes(1));
  const [, init] = fetcher.mock.calls.find(([url, init]) => String(url).includes('machinecapacities') && init?.method === 'POST')!;
  expect(JSON.parse(String(init!.body)).spec.deviceRef).toEqual({ name: 'example-server-b' });
});

const posted = () => JSON.parse(String(fetcher.mock.calls.find(([url, init]) => String(url).includes('machinecapacities') && init?.method === 'POST')![1]!.body));

it("registers into the provider's only usable Location without showing a Location field", async () => {
  serve({ locations: [place('us-central-1'), { ...place('us-east-1'), status: { conditions: [{ type: 'Ready', status: 'False' }] } }] });
  const onRegistered = vi.fn();
  await openForm(onRegistered);
  expect(screen.queryByLabelText('Location')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Register' }));
  await waitFor(() => expect(onRegistered).toHaveBeenCalledTimes(1));
  expect(posted().spec.locationRef).toEqual({ name: 'us-central-1' });
});

it('asks for the Location in one select when the provider has several, and registers there', async () => {
  serve({ locations: [place('us-central-1', 'US Central 1'), place('us-east-1', 'US East 1')] });
  const onRegistered = vi.fn();
  await openForm(onRegistered);
  const select = screen.getByLabelText('Location');
  expect(selectOptions(select).map(option => option.text)).toEqual(['US Central 1', 'US East 1']);
  expect(screen.getByRole('button', { name: 'Register' })).toBeDisabled();
  chooseValue(select, 'us-east-1');
  await waitFor(() => expect(screen.getByRole('button', { name: 'Register' })).toBeEnabled());
  fireEvent.click(screen.getByRole('button', { name: 'Register' }));
  await waitFor(() => expect(onRegistered).toHaveBeenCalledTimes(1));
  expect(posted().spec.locationRef).toEqual({ name: 'us-east-1' });
});

it('blocks registration in one line when no Location is usable', async () => {
  serve({ locations: [] });
  renderDialog();
  const trigger = await screen.findByRole('button', { name: 'Register server' });
  await waitFor(() => expect(trigger).toBeEnabled()); fireEvent.click(trigger);
  expect(await screen.findByTestId('fleet-plugin-register-empty')).toHaveTextContent('No location is ready to place servers in.');
  expect(screen.queryByTestId('fleet-plugin-register-devices')).toBeNull();
  expect(screen.getByRole('button', { name: 'Register' })).toBeDisabled();
});
